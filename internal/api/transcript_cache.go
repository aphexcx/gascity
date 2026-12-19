package api

import (
	"bytes"
	"container/list"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
)

const (
	apiTranscriptCacheMaxEntries = 32
	apiTranscriptCacheMaxBytes   = 32 * 1024 * 1024
	apiTranscriptSampleBytes     = 64
)

type transcriptCacheKey struct {
	sessionID       string
	sessionKey      string
	template        string
	provider        string
	path            string
	format          string
	tail            int
	before          string
	after           string
	includeThinking bool
}

type transcriptFingerprint struct {
	id          transcriptFileID
	size        int64
	modTimeNano int64
	headLen     int
	head        [apiTranscriptSampleBytes]byte
	tailLen     int
	tail        [apiTranscriptSampleBytes]byte
}

func (f transcriptFingerprint) equal(other transcriptFingerprint) bool {
	if !f.id.hasID || !other.id.hasID || f.id.dev != other.id.dev || f.id.ino != other.id.ino {
		return false
	}
	if f.size != other.size || f.modTimeNano != other.modTimeNano {
		return false
	}
	if f.headLen != other.headLen || f.tailLen != other.tailLen {
		return false
	}
	return bytes.Equal(f.head[:f.headLen], other.head[:other.headLen]) &&
		bytes.Equal(f.tail[:f.tailLen], other.tail[:other.tailLen])
}

func fingerprintTranscriptFile(path string) (transcriptFingerprint, bool) {
	f, err := os.Open(path)
	if err != nil {
		return transcriptFingerprint{}, false
	}
	defer f.Close() //nolint:errcheck // read-only stat + sample

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return transcriptFingerprint{}, false
	}
	id := transcriptFileIDFromInfo(info)
	if !id.hasID {
		return transcriptFingerprint{}, false
	}
	size := info.Size()
	fp := transcriptFingerprint{
		id:          id,
		size:        size,
		modTimeNano: info.ModTime().UnixNano(),
	}
	if size > 0 {
		headLen := min(int(size), apiTranscriptSampleBytes)
		if n, err := f.ReadAt(fp.head[:headLen], 0); err == nil || errors.Is(err, io.EOF) {
			fp.headLen = n
		} else {
			return transcriptFingerprint{}, false
		}
		tailLen := min(int(size), apiTranscriptSampleBytes)
		if n, err := f.ReadAt(fp.tail[:tailLen], size-int64(tailLen)); err == nil || errors.Is(err, io.EOF) {
			fp.tailLen = n
		} else {
			return transcriptFingerprint{}, false
		}
	}
	return fp, true
}

type transcriptCacheEntry struct {
	key         transcriptCacheKey
	fingerprint transcriptFingerprint
	resp        sessionTranscriptGetResponse
	approxBytes int
	elem        *list.Element
}

// transcriptResponseCache is a bounded LRU cache of rendered transcript API
// responses validated against the backing file's inode, size, mtime, and
// head/tail byte samples.
type transcriptResponseCache struct {
	mu         sync.Mutex
	entries    map[transcriptCacheKey]*transcriptCacheEntry
	lru        *list.List
	totalBytes int
}

func newTranscriptResponseCache() *transcriptResponseCache {
	return &transcriptResponseCache{
		entries: make(map[transcriptCacheKey]*transcriptCacheEntry),
		lru:     list.New(),
	}
}

func (c *transcriptResponseCache) get(key transcriptCacheKey, current transcriptFingerprint) (sessionTranscriptGetResponse, bool) {
	if c == nil || !current.id.hasID {
		return sessionTranscriptGetResponse{}, false
	}
	key.path = filepath.Clean(key.path)
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return sessionTranscriptGetResponse{}, false
	}
	if !entry.fingerprint.equal(current) {
		c.removeLocked(entry)
		return sessionTranscriptGetResponse{}, false
	}
	if entry.elem != nil {
		c.lru.MoveToFront(entry.elem)
	}
	return entry.resp, true
}

func (c *transcriptResponseCache) put(key transcriptCacheKey, fp transcriptFingerprint, resp sessionTranscriptGetResponse) {
	if c == nil || !fp.id.hasID {
		return
	}
	approx := estimateTranscriptResponseBytes(resp)
	if approx > apiTranscriptCacheMaxBytes {
		return
	}
	key.path = filepath.Clean(key.path)
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.entries[key]; ok {
		c.totalBytes -= existing.approxBytes
		existing.fingerprint = fp
		existing.resp = resp
		existing.approxBytes = approx
		c.totalBytes += approx
		if existing.elem != nil {
			c.lru.MoveToFront(existing.elem)
		}
		c.evictLocked(existing)
		return
	}
	entry := &transcriptCacheEntry{
		key:         key,
		fingerprint: fp,
		resp:        resp,
		approxBytes: approx,
	}
	entry.elem = c.lru.PushFront(entry)
	c.entries[key] = entry
	c.totalBytes += approx
	c.evictLocked(entry)
}

func (c *transcriptResponseCache) removeLocked(entry *transcriptCacheEntry) {
	if entry.elem != nil {
		c.lru.Remove(entry.elem)
		entry.elem = nil
	}
	delete(c.entries, entry.key)
	c.totalBytes -= entry.approxBytes
}

func (c *transcriptResponseCache) evictLocked(keep *transcriptCacheEntry) {
	for (len(c.entries) > apiTranscriptCacheMaxEntries || c.totalBytes > apiTranscriptCacheMaxBytes) && c.lru.Len() > 1 {
		back := c.lru.Back()
		if back == nil {
			break
		}
		victim, _ := back.Value.(*transcriptCacheEntry)
		if victim == nil || victim == keep {
			break
		}
		c.removeLocked(victim)
	}
}

func estimateTranscriptResponseBytes(resp sessionTranscriptGetResponse) int {
	size := 256
	for _, t := range resp.Turns {
		size += len(t.Role) + len(t.Text) + 32
	}
	if resp.Messages != nil {
		for _, m := range *resp.Messages {
			size += len(m.Raw) + 32
		}
	}
	if resp.StructuredMessages != nil {
		for _, sm := range *resp.StructuredMessages {
			size += len(sm.ID) + len(sm.Role) + len(sm.Provider) + len(sm.Timestamp) + len(sm.Model) + 64
			if sm.UserPrompt != nil {
				size += len(sm.UserPrompt.Text) + 32
			}
			if sm.SystemEvent != nil {
				size += len(sm.SystemEvent.Message) + 32
			}
			for _, b := range sm.Blocks {
				size += len(b.Type) + len(b.Text) + len(b.Thinking) + len(b.Signature) + len(b.ID) + len(b.ToolCallID) + len(b.Name) + len(b.Content) + 64
			}
		}
	}
	return size
}
